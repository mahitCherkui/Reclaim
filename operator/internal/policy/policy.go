// Package policy decides how much memory a container should request. It has no
// Kubernetes dependencies and no clock: every input is an argument.
package policy

import (
	"math"
	"time"
)

// Round is the granularity of targets, so tiny changes do not look like new ones.
const Round = 1 << 20

// minRateSpan is the shortest time, in seconds, over which growth is measured.
const minRateSpan = 1.0

// recentWindows is how many windows a peak is remembered at least, to size the next growth.
const recentWindows = 10

// maxSamples bounds how many readings a History keeps.
const maxSamples = 512

// maxBudgetWait keeps an absurd measurement from stopping a policy for good.
const maxBudgetWait = 24 * time.Hour

// Usage is one reading from the agent, in bytes.
type Usage struct {
	Current      int64 // memory.current
	InactiveFile int64 // page cache the kernel can drop
	Reclaimable  int64 // dirty + muzzy allocator pages
	Allocated    int64 // bytes the application holds
	Active       int64 // pages with at least one allocation in them
	ActiveFile   int64 // page cache in use
	Shared       int64 // tmpfs and shared mappings
	Kernel       int64 // page tables, stacks, slab
}

// Needed is the memory the container would still use after a purge. jemalloc also counts free
// pages the kernel never backed, so subtracting them can go too far: never below what the
// application holds, as far as that is backed itself.
func (u Usage) Needed() int64 {
	used := max(0, u.Current-u.InactiveFile)
	return max(used-u.Reclaimable, min(u.Allocated, used))
}

// Bounds are the limits a policy sets.
type Bounds struct {
	Min, Max         int64
	HeadroomPercent  int64
	MinShrinkPercent int64
	GrowAtPercent    int64
}

// Watermark is the usage at which a container with this request must grow.
func (b Bounds) Watermark(request int64) int64 { return request / 100 * b.GrowAtPercent }

// clears is the smallest request whose watermark is 5% above usage. Anything smaller would
// trigger growth as soon as it was applied, and the pod would oscillate.
func (b Bounds) clears(usage int64) float64 {
	return float64(usage) * 1.05 * 100 / float64(b.GrowAtPercent)
}

type sample struct {
	at     time.Time
	needed int64
}

// History remembers need over a sliding window. The zero value is not usable.
type History struct {
	window  time.Duration
	started time.Time
	// samples is a monotonic queue: needed strictly decreases from front to back, so
	// the front is always the maximum. Add is amortized O(1).
	samples []sample

	last sample
	// growth is the fastest observed increase in bytes per second, with the time it was seen.
	growth   float64
	growthAt time.Time
	// recent and older are the highest needs of the current and the previous span of
	// recentWindows windows.
	recent, older int64
	recentSince   time.Time
}

// NewHistory starts an empty history.
func NewHistory(window time.Duration, now time.Time) *History {
	return &History{window: window, started: now, recentSince: now}
}

// SetWindow changes the window without dropping samples.
func (h *History) SetWindow(w time.Duration) { h.window = w }

// Add records a reading. Readings older than the newest one are ignored.
func (h *History) Add(now time.Time, needed int64) {
	if !h.last.at.IsZero() {
		dt := now.Sub(h.last.at).Seconds()
		if dt <= 0 {
			return
		}
		// Readings can be milliseconds apart, where noise would look like a steep climb.
		if rate := float64(needed-h.last.needed) / max(dt, minRateSpan); rate > h.growth || now.Sub(h.growthAt) > h.window {
			h.growth, h.growthAt = max(0, rate), now
		}
	}
	h.last = sample{now, needed}
	if now.Sub(h.recentSince) >= recentWindows*h.window {
		h.recent, h.older, h.recentSince = 0, h.recent, now
	}
	h.recent = max(h.recent, needed)
	for len(h.samples) > 0 && h.samples[len(h.samples)-1].needed <= needed {
		h.samples = h.samples[:len(h.samples)-1]
	}
	// Readings far closer together than the window add nothing but memory, and a broken or hostile agent
	// could send any number of them. A peak is forgotten at most window/maxSamples too early.
	if n := len(h.samples); n == 0 || now.Sub(h.samples[n-1].at) >= h.window/maxSamples {
		h.samples = append(h.samples, h.last)
	}
	h.expire(now)
}

func (h *History) expire(now time.Time) {
	for len(h.samples) > 1 && now.Sub(h.samples[0].at) > h.window {
		h.samples = h.samples[1:]
	}
}

// Full reports whether the history covers a whole window. Shrinking before that would
// ignore demand the operator has not had time to see.
func (h *History) Full(now time.Time) bool { return now.Sub(h.started) >= h.window }

// Peak is the highest need in the window.
func (h *History) Peak() int64 {
	if len(h.samples) == 0 {
		return 0
	}
	return h.samples[0].needed
}

// Recent is the highest need in the last 10 to 20 windows. A shrink forgets a burst after one
// window; this remembers how large it was in case it returns.
func (h *History) Recent() int64 { return max(h.recent, h.older) }

// GrowthRate is the fastest recent increase in bytes per second.
func (h *History) GrowthRate() float64 { return h.growth }

// Target is the request that covers the recent peak plus headroom:
//
//	headroom = max(headroomPercent of peak, fastest growth x reaction time)
//
// It is never so low that the peak itself would trigger growth.
func Target(peak int64, growthRate float64, reaction time.Duration, b Bounds) int64 {
	headroom := math.Max(float64(peak)*float64(b.HeadroomPercent)/100, growthRate*reaction.Seconds())
	return clamp(math.Max(float64(peak)+headroom, b.clears(peak)), b)
}

// WorthShrinking reports whether going from request to target saves enough to act on.
func WorthShrinking(request, target int64, b Bounds) bool {
	return target < request && float64(request-target) >= float64(request)*float64(b.MinShrinkPercent)/100
}

// SafeTarget raises target until current usage is clear of its watermark. This also keeps the
// limit above memory.current, which the kubelet requires. Usage here includes page cache, which
// a purge does not free.
func SafeTarget(target, current int64, b Bounds) int64 {
	return clamp(math.Max(float64(target), b.clears(current)), b)
}

// Grow is the request to move to when usage crosses the watermark: half as much again, or
// ten seconds of growth at the rate just seen, whichever is larger. A fast burst goes
// straight to the maximum; slow growth does not.
func Grow(request, current int64, growthRate float64, b Bounds) int64 {
	want := math.Max(1.5*float64(max(request, current)), float64(current)+10*growthRate)
	return clamp(want, b)
}

// GrowRequest is the request to move to when usage crosses the watermark while the limit stays
// put. The container can use memory up to its limit whatever the request is, so there is no need
// to overshoot: go to the size that covers recent bursts, or a fifth more, and again if that
// proves too small.
func GrowRequest(request, current, recent int64, b Bounds) int64 {
	return max(Target(max(current, recent), 0, 0, b), clamp(1.2*float64(request), b))
}

// minBudget is the CPU, in cores, that shrinking may always use. A percentage of a service that is
// nearly idle would be next to nothing, and idle services are where most memory is wasted.
const minBudget = 0.001

// BudgetWait is how long to wait after a shrink so that its CPU cost stays within percent of what
// the service itself uses. serviceCPU is what it used during the last elapsed time.
func BudgetWait(cost, serviceCPU, elapsed time.Duration, percent int64) time.Duration {
	if percent <= 0 || cost <= 0 {
		return 0
	}
	budget := minBudget
	if elapsed > 0 {
		budget = max(budget, serviceCPU.Seconds()/elapsed.Seconds()*float64(percent)/100)
	}
	return time.Duration(min(cost.Seconds()/budget, maxBudgetWait.Seconds()) * float64(time.Second))
}

func clamp(v float64, b Bounds) int64 {
	if v >= float64(b.Max) {
		return b.Max
	}
	rounded := int64(math.Ceil(v/Round)) * Round
	return min(b.Max, max(b.Min, rounded))
}

// Keep is how much unused memory the allocator may keep when shrinking to target: as much as leaves
// usage 5% clear of the watermark. Only the simulator uses it, to show what it would bring.
func Keep(target, need int64, b Bounds) int64 {
	return max(0, int64(float64(target)*float64(b.GrowAtPercent)/105)-need)
}
