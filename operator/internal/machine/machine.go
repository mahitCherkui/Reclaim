// Package machine is the shrink state machine. It does no I/O: Next takes a state and an
// event and returns the new state and at most one action for the caller to perform.
//
//	Stable -> Purging -> Verifying -> Resizing -> Cooldown -> Stable
//	             |           |            |
//	             +-----------+------------+--> Backoff -> Stable
//
// Growth is accepted in every phase and goes straight to Resizing.
package machine

import (
	"time"

	"github.com/mahitCherkui/reclaim/operator/internal/policy"
)

// maxRegrowthShift caps the oscillation penalty at 16 cooldowns.
const maxRegrowthShift = 4

// Phase is where a pod is in the cycle.
type Phase string

// The phases.
const (
	Stable    Phase = "Stable"
	Purging   Phase = "Purging"
	Verifying Phase = "Verifying"
	Resizing  Phase = "Resizing"
	Cooldown  Phase = "Cooldown"
	Backoff   Phase = "Backoff"
)

// State is everything that must survive an operator restart.
type State struct {
	Phase     Phase
	Reason    string
	Since     time.Time
	NotBefore time.Time // when Cooldown or Backoff ends
	Target    int64     // the request being moved to
	Previous  int64     // the request to restore if a shrink fails
	Growing   bool      // Resizing upward
	Failures  int       // in a row
	ShrunkAt  time.Time // when the last shrink was applied; zero once a growth has followed it
	Regrowths int       // growths in a row that soon followed a shrink
	// ShrinkAfter is when the CPU budget allows the next shrink. The caller sets and checks it.
	ShrinkAfter time.Time
}

// Shrinking reports whether the pod holds one of the policy's shrink slots.
func (s State) Shrinking() bool {
	switch s.Phase {
	case Purging, Verifying:
		return true
	case Resizing:
		return !s.Growing
	}
	return false
}

// Config is the part of a policy the machine needs.
type Config struct {
	Bounds        policy.Bounds
	Cooldown      time.Duration
	ResizeTimeout time.Duration
	BackoffBase   time.Duration
	BackoffMax    time.Duration
}

// Event is an input to Next: Tick, PurgeDone, Failed, Verified or Grow.
type Event interface{ event() }

// Tick is sent on every reconcile.
type Tick struct {
	Request    int64  // the request in the pod spec
	Applied    bool   // the kubelet has applied the spec
	Infeasible bool   // the node can never fit the spec
	Proposal   int64  // the request the policy wants; 0 when unknown
	CanShrink  bool   // history is complete and a shrink slot is free
	Problem    string // why the kubelet has not applied the spec, if it said
}

// PurgeDone reports a finished purge.
type PurgeDone struct{}

// Failed reports that the current action could not be performed.
type Failed struct{ Reason string }

// Verified carries usage read after the purge.
type Verified struct{ Current int64 }

// Grow asks for more memory now.
type Grow struct {
	Request, Target int64
	Reason          string
}

func (Tick) event()      {}
func (PurgeDone) event() {}
func (Failed) event()    {}
func (Verified) event()  {}
func (Grow) event()      {}

// Action is what the caller must do next.
type Action int

// The actions.
const (
	None   Action = iota
	Purge         // ask the agent to purge, then send PurgeDone or Failed
	Verify        // read usage, then send Verified or Failed
	Resize        // set the request to State.Target
	Undo          // set the request back to State.Previous
)

// Next advances the machine.
func Next(s State, e Event, c Config, now time.Time) (State, Action) {
	switch e := e.(type) {
	case Grow:
		next := State{Phase: Resizing, Reason: e.Reason, Since: now, Target: e.Target,
			Previous: e.Request, Growing: true, Regrowths: s.Regrowths, ShrinkAfter: s.ShrinkAfter}
		// A shrink that had to be taken back at once was a mistake. Each one in a row
		// doubles the wait before the next, so a pod cannot oscillate. One burst can take several
		// growths, so only the first after a shrink counts. A calm period clears the penalty.
		calm := func(since time.Time) bool { return now.Sub(since) >= 2*c.Cooldown }
		switch {
		case !s.ShrunkAt.IsZero() && !calm(s.ShrunkAt):
			next.Regrowths++
		case !s.ShrunkAt.IsZero() || calm(s.Since):
			next.Regrowths = 0
		}
		return next, Resize
	case Failed:
		if s.Shrinking() {
			// Nothing to undo: a refused patch changed nothing, and overwriting whatever is there now could
			// destroy a change by somebody else.
			return s.fail(e.Reason, c, now), None
		}
		if s.Growing { // Keep asking: a refused growth is retried on the next event or tick.
			s.Reason = e.Reason
		}
		return s, None
	case PurgeDone:
		if s.Phase == Purging {
			return s.to(Verifying, "Purged", now), Verify
		}
	case Verified:
		if s.Phase == Verifying {
			s.Target = policy.SafeTarget(s.Target, e.Current, c.Bounds)
			if !policy.WorthShrinking(s.Previous, s.Target, c.Bounds) {
				return s.fail("UsageAboveTarget", c, now), None
			}
			return s.to(Resizing, "Shrinking", now), Resize
		}
	case Tick:
		return s.tick(e, c, now)
	}
	return s, None // An event for a phase that has passed, for example after a growth.
}

func (s State) tick(t Tick, c Config, now time.Time) (State, Action) {
	switch s.Phase {
	case Resizing:
		if t.Request != s.Target {
			// Someone else changed the pod. Accept it and wait before acting again.
			return s.rest("ExternalResize", c.Cooldown, now), None
		}
		if t.Applied {
			s.Failures = 0
			if s.Growing {
				return s.rest("Grown", c.Cooldown<<min(s.Regrowths, maxRegrowthShift), now), None
			}
			s.ShrunkAt = now
			return s.rest("Shrunk", c.Cooldown, now), None
		}
		if s.Growing {
			// Never undo a growth: the pod needs it. Only report why it waits.
			s.Reason = "GrowthPending"
			if t.Problem != "" {
				s.Reason = t.Problem
			}
			// The node could not fit the growth and the need has passed: shrink instead of
			// waiting forever with a request nobody can satisfy.
			if now.Sub(s.Since) >= c.ResizeTimeout && t.wantsShrink(c) {
				return s.shrink(t, now), Purge
			}
			return s, None
		}
		if t.Infeasible || now.Sub(s.Since) >= c.ResizeTimeout {
			reason := "ResizeTimeout"
			if t.Problem != "" {
				reason = t.Problem
			}
			return s.fail(reason, c, now), Undo
		}
		return s, None
	case Cooldown, Backoff:
		if now.Before(s.NotBefore) {
			return s, None
		}
		s = s.to(Stable, "", now)
	case Purging, Verifying:
		// These finish within one reconcile. Finding one here means the operator died
		// in between; nothing was changed, so start over.
		s = s.to(Stable, "", now)
	case Stable:
	default:
		s = State{Phase: Stable, Since: now}
	}
	if !t.Applied {
		// A resize this machine did not start, or that an earlier operator did not record.
		return s.rest("ExternalResize", c.Cooldown, now), None
	}
	if t.wantsShrink(c) {
		return s.shrink(t, now), Purge
	}
	return s, None
}

func (t Tick) wantsShrink(c Config) bool {
	return t.CanShrink && t.Proposal > 0 && policy.WorthShrinking(t.Request, t.Proposal, c.Bounds)
}

func (s State) shrink(t Tick, now time.Time) State {
	s = s.to(Purging, "Purging", now)
	s.Target, s.Previous, s.Growing = t.Proposal, t.Request, false
	return s
}

func (s State) to(p Phase, reason string, now time.Time) State {
	s.Phase, s.Reason, s.Since, s.NotBefore = p, reason, now, time.Time{}
	return s
}

func (s State) rest(reason string, d time.Duration, now time.Time) State {
	s = s.to(Cooldown, reason, now)
	s.NotBefore, s.Growing = now.Add(d), false
	return s
}

func (s State) fail(reason string, c Config, now time.Time) State {
	s = s.to(Backoff, reason, now)
	delay := c.BackoffBase << min(s.Failures, 20)
	if delay <= 0 || delay > c.BackoffMax {
		delay = c.BackoffMax
	}
	s.NotBefore = now.Add(delay)
	s.Failures++
	return s
}
