package policy

import (
	"math"
	"slices"
	"time"
)

const (
	levelBase  = float64(1 << 20) // bound of the lowest level
	levelRatio = 1.15             // each level is this much larger than the one below
	levelCount = 100              // up to about 1 TiB
	// gapsKept is how many quiet periods each level remembers. Older ones are forgotten, which is
	// also how a change of rhythm is learned.
	gapsKept = 64
	// minGaps is how many comparable quiet periods it takes to trust them over the window.
	minGaps = 4
)

// Levels learns how long a service stays below each of a fixed series of sizes. A window treats
// every quiet period alike; Levels can tell a pause between two requests from the start of a night.
//
// Add costs O(levels) and the whole structure is a fixed 30 KiB per pod.
type Levels struct {
	started bool
	current int // lowest level that need is below
	runs    [levelCount]levelRun
}

// levelRun is the quiet period under way at one level, and earlier ones.
type levelRun struct {
	since time.Time
	peak  int64 // highest need in this quiet period
	// whole is false for the period that was already under way when observation began: its true
	// length is unknown, so it is not remembered.
	whole bool
	gaps  [gapsKept]float32 // seconds, a ring
	n     int               // ever recorded
}

func levelOf(need int64) int {
	if float64(need) < levelBase {
		return 0
	}
	return min(levelCount-1, int(math.Log(float64(need)/levelBase)/math.Log(levelRatio))+1)
}

// Add records a reading. Readings must be in time order.
func (l *Levels) Add(now time.Time, need int64) {
	level := levelOf(need)
	if !l.started {
		l.started = true
		for i := range l.runs {
			l.runs[i].since = now
		}
		l.current = level
	}
	for i := l.current; i < level; i++ { // Rose above these: their quiet periods end.
		r := &l.runs[i]
		if r.whole {
			r.gaps[r.n%gapsKept] = float32(now.Sub(r.since).Seconds())
			r.n++
		}
	}
	for i := level; i < l.current; i++ { // Fell below these: a quiet period begins.
		r := &l.runs[i]
		r.since, r.peak, r.whole = now, 0, true
	}
	l.current = level
	for i := level; i < levelCount; i++ {
		l.runs[i].peak = max(l.runs[i].peak, need)
	}
}

// remaining lists, in order, how much longer earlier quiet periods lasted once they had reached
// the age of the current one.
func (r *levelRun) remaining(now time.Time, buf []float64) []float64 {
	age := now.Sub(r.since).Seconds()
	for _, g := range r.gaps[:min(r.n, gapsKept)] {
		if left := float64(g) - age; left > 0 {
			buf = append(buf, left)
		}
	}
	slices.Sort(buf)
	return buf
}

// Settled is the highest need to plan for now: that of the lowest level at which shrinking pays.
//
// Every shrink is a ski rental problem. Keeping memory reserved costs rent for as long as the quiet
// period lasts; giving it back costs a fixed price, breakEven, in the same unit: seconds of
// reserving it. Without knowing anything about quiet periods, a fixed wait is the best
// deterministic rule. With earlier ones to go by, the wait with the lowest expected cost can be
// computed, and the shrink is due once that wait is zero.
//
// level is the one that decided, if it was learned. It is unlearned if there were too few earlier periods
// anywhere, and undecided if a level was found not to pay and none above it was learned.
func (l *Levels) Settled(now time.Time, window, breakEven time.Duration) (peak int64, level int) {
	if !l.started {
		return 0, unlearned
	}
	var store [gapsKept]float64
	rejected := false
	// Where nothing was learned, a level counts as settled after a whole window. Its peak can be older than
	// that, so the caller compares it with the peak over the window.
	for i := l.current; i < levelCount; i++ {
		r := &l.runs[i]
		// Where a smaller size was found not to pay, need is expected back above it soon. It is low
		// now, so the peak of this quiet period does not show that; the level itself does.
		plan := r.peak
		if rejected {
			plan = max(plan, l.bound(i))
		}
		left := r.remaining(now, store[:0])
		if len(left) >= minGaps {
			if shrinkNow(left, breakEven.Seconds()) {
				return plan, i
			}
			rejected = true
			continue
		}
		if now.Sub(r.since) >= window {
			if rejected {
				return plan, undecided
			}
			return plan, unlearned
		}
	}
	return l.runs[levelCount-1].peak, undecided
}

const (
	unlearned = -1
	undecided = -2
)

// bound is the most that need can be below level i.
func (l *Levels) bound(i int) int64 { return int64(levelBase * math.Pow(levelRatio, float64(i))) }

// quiet describes the quiet period behind a learned decision.
func (l *Levels) quiet(now time.Time, level int, breakEven time.Duration) (age time.Duration, longer, of int) {
	r := &l.runs[level]
	var store [gapsKept]float64
	left := r.remaining(now, store[:0])
	for _, s := range left {
		if s >= breakEven.Seconds() {
			longer++
		}
	}
	return now.Sub(r.since), longer, len(left)
}

// shrinkNow reports whether shrinking at once is expected to cost no more than any longer wait.
// left is sorted. Waiting until after left[j] costs left[i] for every period that ends by then,
// and left[j] + breakEven for every longer one. O(n).
func shrinkNow(left []float64, breakEven float64) bool {
	n, ended := float64(len(left)), 0.0
	for j, l := range left {
		ended += l
		if (ended+(n-1-float64(j))*(l+breakEven))/n < breakEven {
			return false
		}
	}
	return true
}

// Ends is the share of comparable quiet periods below size that ended within the next lead, and how
// much longer they lasted on average. ok is false when there are too few to say.
func (l *Levels) Ends(now time.Time, size int64, lead time.Duration) (share float64, mean time.Duration, ok bool) {
	i := levelOf(size)
	if !l.started || i < l.current || !l.runs[i].whole {
		return 0, 0, false
	}
	var store [gapsKept]float64
	left := l.runs[i].remaining(now, store[:0])
	if len(left) < minGaps {
		return 0, 0, false
	}
	sum := 0.0
	for _, s := range left {
		sum += s
	}
	soon, _ := slices.BinarySearch(left, lead.Seconds())
	n := float64(len(left))
	return float64(soon) / n, time.Duration(sum / n * float64(time.Second)), true
}
