package policy

import (
	"math"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"
)

var epoch = time.Unix(0, 0)

func at(seconds int) time.Time { return epoch.Add(time.Duration(seconds) * time.Second) }

// bursts feeds an advisor with bursts of 500 MiB at the given gaps, 5 s each, from 60 MiB live.
// It returns the second in which the last burst ended.
func bursts(a *Advisor, start int, gaps ...int) int {
	now := start
	for _, gap := range gaps {
		for range 5 {
			a.Add(at(now), 500*mib)
			now++
		}
		for range gap {
			a.Add(at(now), 60*mib)
			now++
		}
	}
	for range 5 {
		a.Add(at(now), 500*mib)
		now++
	}
	return now
}

func learned(window, breakEven time.Duration) *Advisor {
	a := NewAdvisor(window, epoch)
	a.Adaptive, a.BreakEven = true, breakEven
	return a
}

// shrinksAfter is how long after a burst ends the advisor plans for the quiet level.
func shrinksAfter(t *testing.T, a *Advisor, end int) int {
	t.Helper()
	for s := range 1000 {
		a.Add(at(end+s), 60*mib)
		if a.planned(at(end+s)) <= 60*mib {
			return s
		}
	}
	t.Fatal("never")
	return 0
}

func repeat(n int, gaps ...int) (out []int) {
	for range n {
		out = append(out, gaps...)
	}
	return out
}

func TestLearnedTiming(t *testing.T) {
	const window, breakEven = 100 * time.Second, 30 * time.Second
	for name, c := range map[string]struct {
		gaps   []int
		lo, hi int
	}{
		"long gaps: at once":                         {repeat(6, 300), 0, 1},
		"too few gaps: after the window":             {repeat(3, 300), 98, 101},
		"gaps too short to pay: only once outlasted": {repeat(8, 20), 98, 101},
		"two lengths: once the short one is over":    {repeat(8, 10, 10, 10, 300), 9, 11},
	} {
		a := learned(window, breakEven)
		end := bursts(a, 0, c.gaps...)
		if got := shrinksAfter(t, a, end); got < c.lo || got > c.hi {
			t.Errorf("%s: after %d s, want %d to %d", name, got, c.lo, c.hi)
		}
	}
}

// Without anything learned, the learned rule must be the reactive one.
func TestLevelsWithoutGapsEqualTheWindow(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	a := learned(20*time.Second, time.Hour*24) // Nothing ever pays, and rises are rare enough to stay unlearned.
	a.BreakEven = 0
	need := int64(900 * mib)
	for s := range 200 {
		need -= rng.Int63n(4 * mib) // Falling only: no quiet period ever ends.
		a.Add(at(s), need)
		if s >= 20 {
			if got, want := a.planned(at(s)), a.Peak(); got < want || float64(got) > float64(want)*levelRatio*1.05 {
				t.Fatalf("second %d: planned for %d MiB, peak of the window %d MiB", s, got/mib, want/mib)
			}
		}
	}
}

// shrinkNow must agree with trying out every wait.
func TestShrinkNowIsOptimal(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	for range 5000 {
		left := make([]float64, 1+rng.Intn(20))
		for i := range left {
			left[i] = rng.ExpFloat64() * 40
		}
		slices.Sort(left)
		breakEven := rng.Float64() * 60
		cost := func(wait float64) (sum float64) {
			for _, l := range left {
				if l <= wait {
					sum += l
				} else {
					sum += wait + breakEven
				}
			}
			return sum / float64(len(left))
		}
		best := math.Inf(1)
		for w := 0.0; w < left[len(left)-1]+1; w += 0.5 {
			best = min(best, cost(w))
		}
		for _, l := range left {
			best = min(best, cost(l))
		}
		if got, want := shrinkNow(left, breakEven), cost(0) <= best+1e-9; got != want {
			t.Fatalf("left %v, break-even %.1f: %v, but waiting costs %.3f and shrinking %.3f", left, breakEven, got, best, cost(0))
		}
	}
}

func TestGrowsAheadOfRegularBursts(t *testing.T) {
	b := Bounds{Min: 64 * mib, Max: 1024 * mib, HeadroomPercent: 20, GrowAtPercent: 80, MinShrinkPercent: 10}
	early := func(a *Advisor, end int) int {
		for s := range 400 {
			a.Add(at(end+s), 60*mib)
			if a.GrowAhead(at(end+s), 100*mib, 3*time.Second, true, b) > 0 {
				return s
			}
		}
		return -1
	}
	a := learned(20*time.Second, 10*time.Second)
	a.PreGrow = true
	if got := early(a, bursts(a, 0, repeat(8, 100)...)); got < 95 || got > 99 {
		t.Errorf("burst every 100 s: grew after %d s, want just before", got)
	}
	rng, gaps := rand.New(rand.NewSource(3)), []int{}
	for range 30 {
		gaps = append(gaps, 5+int(100*rng.ExpFloat64()))
	}
	a = learned(20*time.Second, 10*time.Second)
	a.PreGrow = true
	if got := early(a, bursts(a, 0, gaps...)); got >= 0 && got < 100 {
		t.Errorf("random bursts: grew after %d s without a reason", got)
	}
}

func TestWrongPredictionsAreNotActedOn(t *testing.T) {
	b := Bounds{Min: 64 * mib, Max: 1024 * mib, HeadroomPercent: 20, GrowAtPercent: 80, MinShrinkPercent: 10}
	a := learned(20*time.Second, 10*time.Second)
	a.PreGrow = true
	bursts(a, 0, repeat(8, 100)...)
	for range minScored {
		a.outcomes[a.made%scored] = false
		a.made++
	}
	end := bursts(a, 900, 100)
	for s := range 99 {
		a.Add(at(end+s), 60*mib)
		if a.GrowAhead(at(end+s), 100*mib, 3*time.Second, true, b) > 0 {
			t.Fatal("acted on a prediction after four wrong ones")
		}
	}
	if a.expect == 0 {
		t.Error("the prediction must still be scored, or trust can never return")
	}
}

// Small bursts often, large ones rarely: once a large one is over, the size for the small ones is due,
// not the size for the moments between them.
func TestSettledStaysAboveRejectedLevels(t *testing.T) {
	a := learned(200*time.Second, 30*time.Second)
	now := 0
	for range 8 {
		for range 5 {
			a.Add(at(now), 500*mib)
			now++
		}
		for s := range 300 {
			need := int64(60 * mib)
			if s%20 >= 17 {
				need = 100 * mib
			}
			a.Add(at(now), need)
			now++
		}
	}
	for range 5 {
		a.Add(at(now), 500*mib)
		now++
	}
	a.Add(at(now), 60*mib)
	if got := a.planned(at(now)); got < 100*mib || got > 120*mib {
		t.Errorf("planned for %d MiB, want just above the small bursts of 100", got/mib)
	}
	if got := a.Explain(at(now)); strings.Contains(got, " 0 of ") {
		t.Error("the reason contradicts the decision:", got)
	}
}

func TestHistoryIsBounded(t *testing.T) {
	h := NewHistory(time.Minute, epoch)
	for i := range 200_000 { // Falling all the time, a thousand a second.
		h.Add(epoch.Add(time.Duration(i)*time.Millisecond), int64(1<<40-i))
		if len(h.samples) > maxSamples+2 {
			t.Fatalf("%d samples", len(h.samples))
		}
	}
	if got, want := h.Peak(), int64(1<<40-139_999); got < want-200 || got > want+200 {
		t.Errorf("peak is off by %d", got-want)
	}
}

func TestJointPeak(t *testing.T) {
	const each = 1000 * mib
	j := NewJointPeak(240*time.Second, epoch)
	set := func(s int, a, b int64) {
		j.Set(at(s), "a", a, each)
		j.Set(at(s), "b", b, each)
	}
	for s := range 240 { // Two pods that never burst together.
		use := [2]int64{100 * mib, 100 * mib}
		if s%10 == 0 {
			use[s/10%2] = 700 * mib
		}
		set(s, use[0], use[1])
		if got := j.Spare(at(s)); got != 0 {
			t.Fatal("answered before a whole horizon")
		}
	}
	if got := j.Spare(at(240)); got != (2000-800-80)*mib {
		t.Errorf("apart: %d MiB spare", got/mib)
	}
	set(241, 700*mib, 700*mib)
	set(242, 100*mib, 100*mib)
	// Uneven peaks are less certain than even ones, so more than the usual 10% is kept.
	if got := j.Spare(at(400)); got >= (2000-1400-140)*mib {
		t.Errorf("one joint burst: %d MiB spare", got/mib)
	}
	for s := 400; s < 900; s++ {
		set(s, 100*mib, 100*mib)
	}
	if got := j.Spare(at(900)); got != (2000-200-20)*mib {
		t.Errorf("forgotten after the horizon: %d MiB spare", got/mib)
	}
	// A new pod may do anything, so it adds what it uses but not what it could give.
	j.Set(at(900), "new", 300*mib, 5000*mib)
	if got := j.Spare(at(901)); got > (2000-500-50)*mib {
		t.Errorf("a new pod raised it to %d MiB", got/mib)
	}
	j.Remove("a")
	j.Remove("new")
	if got := j.Spare(at(2000)); got != (1000-100-10)*mib {
		t.Errorf("after pods left: %d MiB spare", got/mib)
	}
	j.Remove("b")
	if !j.Empty() || j.sum != 0 {
		t.Error("something was left behind")
	}
}

func TestExplainNamesTheEvidence(t *testing.T) {
	a := learned(100*time.Second, 30*time.Second)
	end := bursts(a, 0, repeat(6, 300)...)
	a.Add(at(end), 60*mib)
	a.Add(at(end+1), 60*mib)
	if got := a.Explain(at(end + 1)); !strings.Contains(got, "6 of 6 earlier quiet periods") || !strings.Contains(got, "60 MiB") {
		t.Error(got)
	}
	a.Adaptive = false
	if got := a.Explain(at(end + 1)); !strings.Contains(got, "in the last 1m40s") {
		t.Error(got)
	}
}
