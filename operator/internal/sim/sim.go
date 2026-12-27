// Package sim replays memory demand against an autoscaling policy without a cluster. The decisions
// are made by the operator's own packages, policy and machine; only the service, the allocator, the
// kubelet and the clock are models. The same input always gives the same result.
package sim

import (
	"time"

	"github.com/mahitCherkui/reclaim/operator/internal/machine"
	"github.com/mahitCherkui/reclaim/operator/internal/policy"
)

const mib = 1 << 20

// Point is the memory a service needs from At on, in bytes.
type Point struct {
	At   time.Duration
	Need int64
}

// Trace is the demand of one service, in time order.
type Trace []Point

// Duration is the time of the last point.
func (t Trace) Duration() time.Duration {
	if len(t) == 0 {
		return 0
	}
	return t[len(t)-1].At
}

// Policy is what is being compared. Zero timings are taken from Defaults.
type Policy struct {
	Bounds            policy.Bounds
	Window, Cooldown  time.Duration
	BreakEven         time.Duration // Cooldown if zero
	ResizeTimeout     time.Duration
	Fixed             bool // the limit stays at the maximum and only the request moves
	Off               bool // never resizes
	Adaptive, PreGrow bool
	// Keep frees only as much as the new size needs. The operator does not do this: see docs/simulation.md.
	Keep bool
}

// World is everything that is not the policy.
type World struct {
	Step      time.Duration // simulation step, and how often usage is compared with the watermark; at most 50 ms with Follow
	Heartbeat time.Duration // how often need is learned
	Sync      time.Duration // how often a shrink is considered
	React     time.Duration // from crossing the watermark to a resize request
	Apply     time.Duration // from a resize request until it is applied
	// When the first sync and the first heartbeat happen. Nobody controls this in reality.
	SyncPhase, BeatPhase time.Duration
	Decay                time.Duration // how fast the allocator returns freed pages by itself; 0 means never
}

// DefaultWorld has the operator's own periods, and latencies like those measured in kind.
func DefaultWorld() World {
	return World{Step: 250 * time.Millisecond, Heartbeat: time.Second, Sync: 5 * time.Second,
		React: 100 * time.Millisecond, Apply: 500 * time.Millisecond}
}

// Sample is the state at one moment, in bytes.
type Sample struct {
	At                   time.Duration
	Need, Usage, Request int64
}

// Result is what a policy cost and what it saved.
type Result struct {
	Reserved, Used float64 // time averages, bytes
	// Short is the time average of usage beyond the request: memory in use that nobody reserved.
	// ShortShare is the share of time there was any.
	Short, ShortShare float64
	Shrinks, Growths  int
	PreGrowths, Hits  int     // growths made ahead of time, and those that were needed soon after
	Faulted           float64 // bytes the service had to fault in
	OverLimit         int     // times need crossed the limit: OOM kills in reality
	Phases            map[machine.Phase]time.Duration
	Samples           []Sample
}

// service is one simulated pod: the application, its allocator, the kubelet and the operator's tracker.
type service struct {
	trace Trace
	p     Policy
	w     World
	cfg   machine.Config
	adv   *policy.Advisor
	state machine.State

	next                   int   // in the trace
	need, held, usage      int64 // now
	request, pending       int64
	applyAt, react, syncAt time.Duration
	over, wake             bool
	res                    Result
	total                  float64
}

func newService(trace Trace, p Policy, w World, at time.Duration) *service {
	now := time.Unix(0, 0).Add(at)
	s := &service{trace: trace, p: p, w: w, request: p.Bounds.Max, syncAt: at + w.SyncPhase,
		cfg: machine.Config{Bounds: p.Bounds, Cooldown: p.Cooldown, ResizeTimeout: p.ResizeTimeout,
			BackoffBase: 10 * time.Second, BackoffMax: 10 * time.Minute},
		adv:   policy.NewAdvisor(p.Window, now),
		state: machine.State{Phase: machine.Stable, Since: now},
		res:   Result{Phases: map[machine.Phase]time.Duration{}}}
	s.adv.Adaptive, s.adv.PreGrow, s.adv.BreakEven = p.Adaptive, p.PreGrow, p.BreakEven
	if p.BreakEven == 0 {
		s.adv.BreakEven = p.Cooldown
	}
	return s
}

// reserved is what the scheduler counts: the larger of the old and the new request until a resize is applied.
func (s *service) reserved() int64 { return max(s.request, s.pending) }

func (s *service) resize(to int64, at time.Duration) { s.pending, s.applyAt = to, at+s.w.Apply }

// step advances to at. grant may raise a shrink's target, as the limit of a node does.
func (s *service) step(at time.Duration, grant func(target int64) int64) {
	now, w := time.Unix(0, 0).Add(at), s.w
	// What the service frees stays with the allocator, and what it needs is taken from there first.
	before, lastUsage := s.need, s.usage
	for s.next < len(s.trace) && s.trace[s.next].At <= at {
		s.need = s.trace[s.next].Need
		s.next++
	}
	if d := s.need - before; d > 0 {
		reuse := min(s.held, d)
		s.held -= reuse
		s.res.Faulted += float64(d - reuse)
	} else {
		s.held -= d
	}
	if w.Decay > 0 {
		s.held -= int64(float64(s.held) * min(1, w.Step.Seconds()/w.Decay.Seconds()))
	}
	s.held = max(0, min(s.held, s.p.Bounds.Max-s.need)) // The limit bounds what the allocator can hold.
	s.usage = s.need + s.held
	limit := s.request
	if s.p.Fixed {
		limit = s.p.Bounds.Max
	}
	if s.need > limit && !s.over { // A kill ends the burst, so the rest of it cannot cause another.
		s.over = true
		s.res.OverLimit++
	} else if s.need < before {
		s.over = false
	}
	if s.pending > 0 && at >= s.applyAt {
		s.request, s.pending, s.wake = s.pending, 0, true // The pod's status changes, which starts a reconcile.
	}
	beat := (at-w.BeatPhase)%w.Heartbeat == 0
	if beat {
		s.adv.Add(now, s.need)
	}
	if !s.p.Off {
		s.grow(at, now, beat, max(0, float64(s.usage-lastUsage)/w.Step.Seconds()))
		if s.wake || at >= s.syncAt {
			s.wake, s.syncAt = false, at+w.Sync
			s.reconcile(at, now, grant)
		}
	}

	dt, reserved := w.Step.Seconds(), s.reserved()
	s.total += dt
	s.res.Reserved += float64(reserved) * dt
	s.res.Used += float64(s.usage) * dt
	if s.usage > reserved {
		s.res.Short += float64(s.usage-reserved) * dt
		s.res.ShortShare += dt
	}
	s.res.Phases[s.state.Phase] += w.Step
}

// size is the request in the pod's spec, applied or not.
func (s *service) size() int64 {
	if s.pending > 0 {
		return s.pending
	}
	return s.request
}

func (s *service) grow(at time.Duration, now time.Time, beat bool, rate float64) {
	b, size := s.cfg.Bounds, s.size()
	to := func(target int64, reason string) bool {
		if target <= size {
			return false
		}
		s.state, _ = machine.Next(s.state, machine.Grow{Request: size, Target: target, Reason: reason}, s.cfg, now)
		s.resize(target, at)
		s.res.Growths++
		return true
	}
	if s.usage < b.Watermark(size) || size >= b.Max {
		s.react = at + s.w.React
	} else if at+s.w.Step > s.react {
		s.adv.Add(now, s.usage)
		if to(s.adv.GrowTarget(size, s.usage, rate, s.p.Fixed, b), "Pressure") {
			return
		}
	}
	if beat && to(s.adv.GrowAhead(now, size, 2*(s.w.Apply+s.w.React+s.w.Heartbeat), s.p.Fixed, b), "Predicted") {
		s.res.PreGrowths++
	}
}

func (s *service) reconcile(at time.Duration, now time.Time, grant func(int64) int64) {
	phase, b := s.state.Phase, s.cfg.Bounds
	tick := machine.Tick{Request: s.size(), Applied: s.pending == 0}
	if s.adv.Full(now) {
		tick.Proposal, tick.CanShrink = s.adv.Target(now, s.w.Apply, s.p.Fixed, b), true
		if grant != nil && policy.WorthShrinking(tick.Request, tick.Proposal, b) {
			tick.Proposal = grant(tick.Proposal)
		}
	}
	var action machine.Action
	s.state, action = machine.Next(s.state, tick, s.cfg, now)
	switch action {
	case machine.Purge: // Purge, verify and resize fit into one reconcile.
		keep := int64(0)
		if s.p.Keep {
			keep = policy.Keep(s.state.Target, s.need, b)
		}
		s.held = min(s.held, keep)
		s.usage = s.need + s.held
		s.state, _ = machine.Next(s.state, machine.PurgeDone{}, s.cfg, now)
		s.state, action = machine.Next(s.state, machine.Verified{Current: s.usage}, s.cfg, now)
		if action == machine.Resize {
			s.resize(s.state.Target, at)
			s.res.Shrinks++
		}
	case machine.Undo:
		s.resize(s.state.Previous, at)
	}
	s.wake = s.state.Phase != phase
}

func (s *service) result() Result {
	r := s.res
	if s.total > 0 {
		r.Reserved, r.Used, r.Short, r.ShortShare = r.Reserved/s.total, r.Used/s.total, r.Short/s.total, r.ShortShare/s.total
	}
	_, r.Hits = s.adv.Score()
	return r
}

// Phases replays a trace 16 times, moving only the first sync and the first heartbeat. How much the
// results differ is how much of an outcome is chance: a real operator meets a burst at any point of
// its cycles.
func Phases(trace Trace, p Policy, w World) (out []Result) {
	const n = 4
	for i := range time.Duration(n) {
		for j := range time.Duration(n) {
			w.SyncPhase = w.Sync * i / n
			w.BeatPhase = (w.Heartbeat * j / n).Truncate(w.Step)
			out = append(out, Run(trace, p, w, false))
		}
	}
	return out
}

// followStep is how often the operator compares usage with the watermark under Follow. A coarser step makes
// growth late and kills up.
const followStep = 50 * time.Millisecond

// Run replays one trace.
func Run(trace Trace, p Policy, w World, keepSamples bool) Result {
	if !p.Fixed && !p.Off {
		w.Step = min(w.Step, followStep)
	}
	s := newService(trace, p, w, 0)
	for at := time.Duration(0); at <= trace.Duration(); at += w.Step {
		s.step(at, nil)
		if keepSamples && at%w.Heartbeat == 0 {
			s.res.Samples = append(s.res.Samples, Sample{at, s.need, s.usage, s.reserved()})
		}
	}
	return s.result()
}
