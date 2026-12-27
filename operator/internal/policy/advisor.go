package policy

import (
	"fmt"
	"time"
)

const (
	// aheadShare is how many of the comparable quiet periods must have ended within the lead time
	// for a growth ahead of a burst.
	aheadShare = 0.5
	// Predictions are scored, and only acted on while enough of the last ones were right.
	scored    = 8
	minScored = 4
)

// Advisor turns readings into sizes. The operator and the simulator both use it, so that what is
// simulated is what runs. The zero value is not usable.
type Advisor struct {
	*History
	levels *Levels // nil until something is to be learned
	// Adaptive learns from the service's own rhythm when a shrink pays, instead of always waiting
	// for a whole window.
	Adaptive bool
	// PreGrow raises the request shortly before a burst that comes at regular intervals.
	PreGrow bool
	// BreakEven is how long memory must stay unused for a shrink to be worth its price.
	BreakEven time.Duration

	// The prediction waiting for its outcome.
	expect   int64
	acted    bool // whether the request grew for it
	expectBy time.Time
	outcomes [scored]bool
	made     int
	acts     int // of those, the ones the request grew for
	hits     int // and that came true
}

// NewAdvisor starts with no history.
func NewAdvisor(window time.Duration, now time.Time) *Advisor {
	return &Advisor{History: NewHistory(window, now)}
}

// Add records what the service needs.
func (a *Advisor) Add(now time.Time, needed int64) {
	if !a.last.at.IsZero() && !now.After(a.last.at) {
		return
	}
	a.History.Add(now, needed)
	if a.levels == nil && (a.Adaptive || a.PreGrow) {
		a.levels = &Levels{}
	}
	if a.levels != nil {
		a.levels.Add(now, needed)
	}
	if a.expect == 0 {
		return
	}
	hit := needed >= a.expect
	if hit || now.After(a.expectBy) {
		a.outcomes[a.made%scored] = hit
		a.made++
		if a.acted {
			a.acts++
			if hit {
				a.hits++
			}
		}
		a.expect = 0
	}
}

// Score is how many growths ahead of a burst have been checked and how many were followed by it.
func (a *Advisor) Score() (made, hits int) { return a.acts, a.hits }

func (a *Advisor) trusted() bool {
	n, right := min(a.made, scored), 0
	for _, ok := range a.outcomes[:n] {
		if ok {
			right++
		}
	}
	return n < minScored || 2*right >= n
}

func (a *Advisor) planned(now time.Time) int64 {
	if a.Adaptive && a.levels != nil {
		peak, level := a.levels.Settled(now, a.window, a.BreakEven)
		if level == unlearned { // Then this is exactly the reactive strategy.
			return min(peak, a.Peak())
		}
		return peak
	}
	return a.Peak()
}

// Explain says in one clause why the need planned for is what it is.
func (a *Advisor) Explain(now time.Time) string {
	if a.Adaptive && a.levels != nil {
		if peak, level := a.levels.Settled(now, a.window, a.BreakEven); level >= 0 {
			age, longer, of := a.levels.quiet(now, level, a.BreakEven)
			return fmt.Sprintf("planning for %d MiB: need stayed below that for %s, and %d of %d earlier quiet periods that reached this age lasted at least %s more",
				peak>>20, age.Round(time.Second), longer, of, a.BreakEven)
		}
	}
	return fmt.Sprintf("need did not exceed %d MiB in the last %s", a.planned(now)>>20, a.window)
}

// Target is the request to shrink to.
func (a *Advisor) Target(now time.Time, reaction time.Duration, fixed bool, b Bounds) int64 {
	peak, rate := a.planned(now), a.GrowthRate()
	if fixed {
		rate = 0 // Room to grow into while a resize is pending matters only if the limit moves too.
	}
	return Target(peak, rate, reaction, b)
}

// GrowTarget is the request to move to when usage has crossed the watermark.
func (a *Advisor) GrowTarget(request, current int64, rate float64, fixed bool, b Bounds) int64 {
	if fixed {
		return GrowRequest(request, current, a.Recent(), b)
	}
	return Grow(request, current, rate, b)
}

// GrowAhead is a larger request if a burst is expected, and 0 otherwise.
//
// With a fixed limit a late growth only leaves memory unreserved for a moment, so it waits until the
// burst is probably less than lead away. With a limit that follows, a late growth kills the
// container. There it grows as soon as the quiet period is expected to last less than BreakEven: from
// then on being small no longer pays. Settled agrees, so the pod is not shrunk again meanwhile.
func (a *Advisor) GrowAhead(now time.Time, request int64, lead time.Duration, fixed bool, b Bounds) int64 {
	if !a.PreGrow || a.levels == nil || a.expect != 0 {
		return 0
	}
	mark := b.Watermark(request)
	share, mean, ok := a.levels.Ends(now, mark, lead)
	due := share >= aheadShare
	if !fixed {
		due, lead = due || mean < a.BreakEven, max(lead, a.BreakEven)
	}
	target := Target(a.Recent(), 0, 0, b)
	if !ok || !due || target <= request {
		return 0
	}
	// Remembered even while predictions are not trusted, so that they can earn trust again.
	a.expect, a.expectBy = mark, now.Add(2*lead)
	a.acted = a.trusted()
	if !a.acted {
		return 0
	}
	return target
}
