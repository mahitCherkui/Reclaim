// Package diagnose names the most likely reason why a container's memory grows. It sees totals, not
// allocations, so what it gives is evidence for a person to follow up, never proof of a leak.
package diagnose

import (
	"cmp"
	"math"
	"slices"
	"time"
)

// Sample is one reading, in bytes.
type Sample struct {
	Current     int64 // container usage
	Allocated   int64 // held by the application, rounded up to jemalloc's size classes
	Active      int64 // pages with at least one allocation in them
	Reclaimable int64 // free pages the allocator keeps
	File        int64 // page cache
	Shared      int64 // tmpfs and shared mappings
	Kernel      int64 // page tables, sockets, slab
}

// parts splits usage by who holds it. They add up to Current unless jemalloc counts pages that the
// kernel never backed.
func (s Sample) parts() [partCount]float64 {
	fragments := max(0, s.Active-s.Allocated)
	return [partCount]float64{float64(s.Allocated), float64(fragments), float64(s.Reclaimable), float64(s.File), float64(s.Shared), float64(s.Kernel),
		float64(max(0, s.Current-s.Allocated-fragments-s.Reclaimable-s.File-s.Shared-s.Kernel))}
}

const (
	application = iota
	fragments
	retained
	cache
	shared
	kernel
	outside
	partCount
)

// Cause is what a growth looks like.
type Cause string

// The causes.
const (
	Learning          Cause = "Learning"          // too little data
	Steady            Cause = "Steady"            // no growth worth naming
	Growing           Cause = "Growing"           // the application holds more than before; too early to say whether it stops
	PossibleLeak      Cause = "PossibleLeak"      // the application holds more and more, even when quiet
	WorkingSet        Cause = "WorkingSet"        // the application came to hold more, then stopped growing
	Spikes            Cause = "Spikes"            // peaks grow, but what is held between them does not
	Fragmentation     Cause = "Fragmentation"     // pages kept by a few small allocations each
	AllocatorRetained Cause = "AllocatorRetained" // free pages the allocator has not returned
	PageCache         Cause = "PageCache"         // files; the kernel takes them back when needed
	SharedMemory      Cause = "SharedMemory"      // tmpfs, such as /dev/shm, and shared mappings
	KernelMemory      Cause = "KernelMemory"      // page tables, sockets, open files
	OutsideHeap       Cause = "OutsideHeap"       // stacks, mmap, or another allocator
)

// Causes lists every cause, for metrics.
var Causes = []Cause{Learning, Steady, Growing, PossibleLeak, WorkingSet, Spikes, Fragmentation, AllocatorRetained, PageCache, SharedMemory, KernelMemory, OutsideHeap}

// Finding is a diagnosis and its evidence.
type Finding struct {
	Cause Cause
	// Confidence is from 0 to 1: how unlikely the trend is by chance, times the share of the growth
	// that the cause explains. It is not the probability that the cause is right.
	Confidence float64
	Growth     int64         // bytes over Span
	PerHour    int64         // bytes, at the present rate
	Span       time.Duration // observed so far
}

const (
	bucketCount = 64
	minBuckets  = 24
	minGrowth   = 0.10 // of the level at the start
	minBytes    = 16 << 20
	certain     = 0.95 // needed to call something a trend
	day         = 24 * time.Hour
	// unproven caps the confidence in a leak until a whole day was seen: many services hold more and
	// more memory every morning.
	unproven = 0.9
	// persists is how many times longer than at first sight growth must go on to be called a leak. The
	// operator looks every 30 seconds, and among thousands of looks at memory that only wanders, some
	// always see a trend. Such a trend does not last until twice as much was seen.
	persists = 2
	// lapse is how much longer than at the last such look a container may be observed before the count starts
	// again: noise hides a real leak now and then.
	lapse = 1.25
)

type bucket struct {
	low  [partCount]float64
	high float64 // of the application
	n    int
}

// Recorder keeps the shape of a container's whole life in 64 buckets. When they are full, neighbors
// are merged and each covers twice the time, so memory and cost are constant and a slow leak still
// shows after weeks.
type Recorder struct {
	width   time.Duration
	started time.Time
	buckets []bucket
	// suspected is how long the container had been observed when the present growth first looked like a leak.
	// last is how long when it last did.
	suspected, last time.Duration
}

// NewRecorder starts with buckets of width.
func NewRecorder(width time.Duration) *Recorder { return &Recorder{width: width} }

// Add records a reading. Readings must be in time order.
func (r *Recorder) Add(now time.Time, s Sample) {
	if r.started.IsZero() {
		r.started = now
	}
	index := int(now.Sub(r.started) / r.width)
	for index >= bucketCount {
		for i := range (len(r.buckets) + 1) / 2 {
			b := r.buckets[2*i]
			if 2*i+1 < len(r.buckets) {
				b = merge(b, r.buckets[2*i+1])
			}
			r.buckets[i] = b
		}
		r.buckets = r.buckets[:(len(r.buckets)+1)/2]
		r.width *= 2
		index = int(now.Sub(r.started) / r.width)
	}
	for len(r.buckets) <= index {
		r.buckets = append(r.buckets, bucket{})
	}
	p := s.parts()
	r.buckets[index] = merge(r.buckets[index], bucket{low: p, high: p[application], n: 1})
}

func merge(a, b bucket) bucket {
	switch {
	case a.n == 0:
		return b
	case b.n == 0:
		return a
	}
	// Work fills the holes between allocations for a moment, so the lowest number of holes says how busy the
	// service was. What counts is how many there are when the application holds least.
	holes := a.low[fragments]
	if b.low[application] < a.low[application] {
		holes = b.low[fragments]
	}
	for i := range a.low {
		a.low[i] = min(a.low[i], b.low[i])
	}
	a.low[fragments] = holes
	a.high = max(a.high, b.high)
	a.n += b.n
	return a
}

// Diagnose names the cause that explains most of the growth. A leak is only named once the trend has
// lasted over many looks, so call it regularly. O(buckets²).
func (r *Recorder) Diagnose() Finding {
	f := r.look()
	switch {
	case f.Cause != PossibleLeak:
		return f
	case float64(f.Span) > lapse*float64(r.last):
		r.suspected = f.Span
	}
	r.last = f.Span
	if f.Span < persists*r.suspected {
		f.Cause = Growing
	}
	return f
}

// look judges by what was recorded so far.
//
// It looks at the lowest value in each bucket: what is still held when the service is quiet. Bursts
// come and go there without a trace. The trend test (Mann-Kendall) uses only the order of the
// values and the slope (Theil-Sen) is a median, so neither assumes a distribution nor
// follows an outlier.
func (r *Recorder) look() Finding {
	// The newest bucket is not complete: its low may still fall.
	var full []bucket
	for _, b := range r.buckets[:max(0, len(r.buckets)-1)] {
		if b.n > 0 {
			full = append(full, b)
		}
	}
	f := Finding{Cause: Learning, Span: time.Duration(len(full)) * r.width}
	if len(full) < minBuckets {
		return f
	}
	series := func(get func(bucket) float64) []float64 {
		out := make([]float64, len(full))
		for i, b := range full {
			out[i] = get(b)
		}
		return out
	}
	start, grown, total := 0.0, [partCount]float64{}, 0.0
	var trust [partCount]float64
	for p := range partCount {
		s := series(func(b bucket) float64 { return b.low[p] })
		start += s[0]
		trust[p] = rising(s)
		if trust[p] >= certain {
			grown[p] = max(0, median(s[len(s)-len(s)/6:])-median(s[:len(s)/6]))
		}
		total += grown[p]
	}
	hourly := func(bytes float64) int64 { return int64(bytes / r.width.Hours()) }
	enough := func(growth, level float64) bool { return growth >= max(minBytes, minGrowth*level) }
	top := 0
	for p := range partCount {
		if grown[p] > grown[top] {
			top = p
		}
	}
	if enough(total, start) {
		f.Growth, f.Confidence = int64(total), trust[top]*grown[top]/total
		low := series(func(b bucket) float64 { return b.low[top] })
		recent := low[len(low)-len(low)/3:]
		f.PerHour = hourly(max(0, slope(recent)))
		if top != application {
			f.Cause = [partCount]Cause{fragments: Fragmentation, retained: AllocatorRetained, cache: PageCache, shared: SharedMemory, kernel: KernelMemory, outside: OutsideHeap}[top]
			return f
		}
		// A leak does not stop. A cache that fills up or a service that warms up does.
		if rising(recent) >= certain && slope(recent) >= slope(low)/4 {
			f.Cause = PossibleLeak
			if f.Span < day {
				f.Confidence = min(f.Confidence, unproven)
			}
			return f
		}
		f.Cause = WorkingSet
		return f
	}
	highs := series(func(b bucket) float64 { return b.high })
	if t := rising(highs); t >= certain {
		if growth := median(highs[len(highs)-len(highs)/6:]) - median(highs[:len(highs)/6]); enough(growth, highs[0]) {
			f.Cause, f.Confidence, f.Growth, f.PerHour = Spikes, t, int64(growth), hourly(max(0, slope(highs)))
			return f
		}
	}
	// A small but clear trend stays visible in the rate and lowers the confidence.
	f.Cause, f.Confidence, f.Growth = Steady, 1-min(1, total/max(minBytes, minGrowth*start)), int64(total)
	if grown[top] > 0 {
		f.PerHour = hourly(max(0, slope(series(func(b bucket) float64 { return b.low[top] }))))
	}
	return f
}

// rising is the confidence that the series tends upward: the one-sided Mann-Kendall test with
// correction for ties, and for memory that wanders. A value close to the one before it is not new
// evidence, so the variance grows with the autocorrelation (Hamed and Rao, 1998). Nearly equal values count as ties, because a few pages are no trend.
func rising(x []float64) float64 {
	n := float64(len(x))
	sorted := slices.Sorted(slices.Values(x))
	step := max(1<<18, 0.002*sorted[len(sorted)-1])
	round := func(v float64) float64 { return math.Round(v / step) }
	score, ties := 0.0, 0.0
	for i := range x {
		for j := i + 1; j < len(x); j++ {
			switch a, b := round(x[i]), round(x[j]); {
			case b > a:
				score++
			case b < a:
				score--
			}
		}
	}
	for i := 0; i < len(sorted); {
		j := i
		for j < len(sorted) && round(sorted[j]) == round(sorted[i]) {
			j++
		}
		t := float64(j - i)
		ties += t * (t - 1) * (2*t + 5)
		i = j
	}
	variance := (n*(n-1)*(2*n+5) - ties) / 18
	variance *= inflation(x)
	if variance <= 0 || score <= 0 {
		return 0
	}
	return 0.5 * (1 + math.Erf((score-1)/math.Sqrt(2*variance)))
}

// inflation is how much more the score varies than it would if the values were independent. It uses
// the autocorrelation of the ranks once the trend itself is taken out.
func inflation(x []float64) float64 {
	n, b := len(x), slope(x)
	rest := make([]float64, n)
	for i, v := range x {
		rest[i] = v - b*float64(i)
	}
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(i, j int) int { return cmp.Compare(rest[i], rest[j]) })
	rank := make([]float64, n)
	for r, i := range order {
		rank[i] = float64(r) - float64(n-1)/2
	}
	product := func(lag int) (sum float64) {
		for i := lag; i < n; i++ {
			sum += rank[i] * rank[i-lag]
		}
		return sum
	}
	total, f := product(0), float64(n)
	extra := 0.0
	for lag := 1; lag < n/2; lag++ {
		r := product(lag) / total
		if r < 1.65/math.Sqrt(f) { // The first one that could be chance ends the memory.
			break
		}
		k := f - float64(lag)
		extra += k * (k - 1) * (k - 2) * r
	}
	return 1 + 2/(f*(f-1)*(f-2))*extra
}

// slope is the median slope between all pairs of points, per bucket.
func slope(x []float64) float64 {
	var all []float64
	for i := range x {
		for j := i + 1; j < len(x); j++ {
			all = append(all, (x[j]-x[i])/float64(j-i))
		}
	}
	return median(all)
}

func median(x []float64) float64 {
	if len(x) == 0 {
		return 0
	}
	s := slices.Sorted(slices.Values(x))
	return (s[(len(s)-1)/2] + s[len(s)/2]) / 2
}
