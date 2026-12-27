package policy

import (
	"math/rand"
	"testing"
	"testing/quick"
	"time"
)

const mib = 1 << 20

var (
	t0     = time.Unix(1000, 0)
	bounds = Bounds{Min: 128 * mib, Max: 1024 * mib, HeadroomPercent: 20, MinShrinkPercent: 10, GrowAtPercent: 80}
)

func TestNeeded(t *testing.T) {
	if got := (Usage{Current: 500, InactiveFile: 50, Reclaimable: 300}).Needed(); got != 150 {
		t.Errorf("got %d, want 150", got)
	}
	// jemalloc counts free pages the kernel never backed. Seen in a real run, in MiB.
	if got := (Usage{Current: 640, Reclaimable: 612, Allocated: 67}).Needed(); got != 67 {
		t.Errorf("got %d, want 67", got)
	}
	// Allocated but never touched memory is not in use.
	if got := (Usage{Current: 100, InactiveFile: 10, Allocated: 5000}).Needed(); got != 90 {
		t.Errorf("got %d, want 90", got)
	}
}

func TestTarget(t *testing.T) {
	for _, c := range []struct {
		name     string
		peak     int64
		rate     float64
		reaction time.Duration
		want     int64
	}{
		{"clears its own watermark", 500 * mib, 0, time.Second, 657 * mib},
		{"growth headroom wins", 500 * mib, 200 * mib, time.Second, 700 * mib},
		{"clamped to min", 1 * mib, 0, 0, 128 * mib},
		{"clamped to max", 1000 * mib, 0, 0, 1024 * mib},
		{"rounded up", 600*mib + 1, 0, 0, 788 * mib},
	} {
		if got := Target(c.peak, c.rate, c.reaction, bounds); got != c.want {
			t.Errorf("%s: got %d MiB, want %d MiB", c.name, got/mib, c.want/mib)
		}
	}
}

func TestPercentHeadroom(t *testing.T) {
	b := bounds
	b.HeadroomPercent = 50
	if got := Target(500*mib, 0, 0, b); got != 750*mib {
		t.Errorf("got %d MiB, want 750", got/mib)
	}
}

func TestWorthShrinking(t *testing.T) {
	for _, c := range []struct {
		request, target int64
		want            bool
	}{{1000, 900, true}, {1000, 901, false}, {1000, 1000, false}, {1000, 1100, false}} {
		if got := WorthShrinking(c.request, c.target, bounds); got != c.want {
			t.Errorf("%d -> %d: got %v", c.request, c.target, got)
		}
	}
}

func TestGrow(t *testing.T) {
	if got := Grow(200*mib, 150*mib, 0, bounds); got != 300*mib {
		t.Errorf("slow growth: got %d MiB, want 300", got/mib)
	}
	if got := Grow(200*mib, 150*mib, 100*mib, bounds); got != 1024*mib {
		t.Errorf("fast burst: got %d MiB, want the maximum", got/mib)
	}
}

func TestGrowRequest(t *testing.T) {
	for _, c := range []struct {
		name                     string
		request, current, recent int64
		want                     int64
	}{
		{"covers a burst seen before", 160, 130, 460, 604},
		{"covers usage beyond any burst", 160, 460, 200, 604},
		{"at least a fifth more", 500, 400, 0, 600},
		{"never above the maximum", 1000, 900, 900, 1024},
	} {
		if got := GrowRequest(c.request*mib, c.current*mib, c.recent*mib, bounds); got != c.want*mib {
			t.Errorf("%s: got %d MiB, want %d", c.name, got/mib, c.want)
		}
	}
}

func TestRecentOutlivesTheWindowButNotForever(t *testing.T) {
	h := NewHistory(10*time.Second, t0)
	h.Add(t0, 900)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	for s := 1; s < 100; s++ {
		h.Add(at(s), 100)
	}
	if h.Peak() != 100 || h.Recent() != 900 {
		t.Errorf("peak %d, recent %d; want 100, 900", h.Peak(), h.Recent())
	}
	for s := 100; s <= 200; s++ {
		h.Add(at(s), 100)
	}
	if h.Recent() != 100 {
		t.Errorf("recent = %d after 20 windows, want 100", h.Recent())
	}
}

func TestHistoryWindow(t *testing.T) {
	h := NewHistory(10*time.Second, t0)
	h.Add(t0, 900)
	h.Add(t0.Add(5*time.Second), 100)
	if h.Peak() != 900 || h.Full(t0.Add(9*time.Second)) {
		t.Error("the peak should be remembered and the window not yet full")
	}
	h.Add(t0.Add(11*time.Second), 200)
	if h.Peak() != 200 || !h.Full(t0.Add(11*time.Second)) {
		t.Errorf("peak = %d, want 200 once the old sample expires", h.Peak())
	}
	h.Add(t0, 9999)
	if h.Peak() != 200 {
		t.Error("a late reading must be ignored")
	}
}

func TestHistoryGrowthRate(t *testing.T) {
	h := NewHistory(time.Minute, t0)
	h.Add(t0, 100)
	h.Add(t0.Add(2*time.Second), 300)
	h.Add(t0.Add(3*time.Second), 0)
	if h.GrowthRate() != 100 {
		t.Errorf("got %v, want 100", h.GrowthRate())
	}
}

func TestReadingsMillisecondsApartAreNotSteepGrowth(t *testing.T) {
	h := NewHistory(time.Minute, t0)
	h.Add(t0, 41*mib)
	h.Add(t0.Add(50*time.Millisecond), 77*mib)
	if got := h.GrowthRate(); got != 36*mib {
		t.Errorf("got %v MiB/s, want 36", got/mib)
	}
}

// Properties that must hold for any input.
func TestProperties(t *testing.T) {
	checkN := func(name string, count int, f any) {
		if err := quick.Check(f, &quick.Config{MaxCount: count}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	check := func(name string, f any) { checkN(name, 5000, f) }
	inBounds := func(v int64) bool { return v >= bounds.Min && v <= bounds.Max }
	check("targets stay in bounds", func(peak, current uint32, rate uint32, ms uint16) bool {
		p, c, r := int64(peak), int64(current), float64(rate)
		return inBounds(Target(p, r, time.Duration(ms)*time.Millisecond, bounds)) &&
			inBounds(SafeTarget(p, c, bounds)) && inBounds(Grow(p, c, r, bounds))
	})
	check("target covers the peak", func(peak uint32) bool {
		p := int64(peak) % bounds.Max
		return Target(p, 0, 0, bounds) >= p
	})
	check("target never falls when need rises", func(a, b uint32) bool {
		lo, hi := min(int64(a), int64(b)), max(int64(a), int64(b))
		return Target(lo, 0, 0, bounds) <= Target(hi, 0, 0, bounds)
	})
	check("a new target never triggers growth by itself", func(target, usage uint32) bool {
		safe := SafeTarget(int64(target), int64(usage), bounds)
		peak := Target(int64(usage), 0, 0, bounds)
		return (safe == bounds.Max || bounds.Watermark(safe) > int64(usage)) &&
			(peak == bounds.Max || bounds.Watermark(peak) > int64(usage))
	})
	check("growing never shrinks", func(request, current uint32) bool {
		r := min(int64(request), bounds.Max)
		return Grow(r, int64(current), 0, bounds) >= r
	})
	check("growing the request always helps and clears its watermark", func(request, current, recent uint32) bool {
		r, c := min(int64(request), bounds.Max), int64(current)
		got := GrowRequest(r, c, int64(recent), bounds)
		return inBounds(got) && (got == bounds.Max || got > r && bounds.Watermark(got) > c)
	})
	checkN("the queue agrees with a full scan", 300, func(seed int64) bool {
		rng := rand.New(rand.NewSource(seed))
		h, now := NewHistory(20*time.Second, t0), t0
		var all []sample
		for range 200 {
			now = now.Add(time.Duration(1+rng.Intn(3000)) * time.Millisecond)
			v := int64(rng.Intn(1000))
			h.Add(now, v)
			all = append(all, sample{now, v})
			var least, most int64 // Close readings are thinned out, so a peak may go this much early.
			for _, s := range all {
				if age := now.Sub(s.at); age <= 20*time.Second {
					most = max(most, s.needed)
					if age <= 20*time.Second-20*time.Second/maxSamples {
						least = max(least, s.needed)
					}
				}
			}
			if h.Peak() < least || h.Peak() > most {
				return false
			}
		}
		return true
	})
}

func TestBudgetWait(t *testing.T) {
	for _, c := range []struct {
		name               string
		cost, cpu, elapsed time.Duration
		percent            int64
		want               time.Duration
	}{
		{"no budget", time.Second, time.Second, time.Second, 0, 0},
		{"an old agent reports no cost", 0, time.Second, time.Second, 2, 0},
		{"2% of half a core", 100 * time.Millisecond, 30 * time.Second, time.Minute, 2, 10 * time.Second},
		{"an idle service may use a millicore", 100 * time.Millisecond, 0, time.Minute, 2, 100 * time.Second},
		{"unknown usage", 100 * time.Millisecond, 0, 0, 2, 100 * time.Second},
		{"never for good", time.Hour, 0, time.Minute, 1, 24 * time.Hour},
	} {
		if got := BudgetWait(c.cost, c.cpu, c.elapsed, c.percent); got.Round(time.Millisecond) != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
